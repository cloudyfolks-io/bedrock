package agent

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
)

func fakeInventory(ctx context.Context, _ host.Exec, _ string) (v1alpha1.Inventory, error) {
	return v1alpha1.Inventory{CPU: v1alpha1.CPUInfo{Cores: 4}, MemoryBytes: 1 << 30}, nil
}

func newDeps(exec *host.FakeExec, now time.Time) Deps {
	return Deps{Exec: exec, Root: "/nonexistent", Node: "node-a", Now: func() time.Time { return now }, Interval: time.Hour, Inventory: fakeInventory, Apply: hostruntime.Apply, Guard: hostruntime.GuardLegs, Version: "test", Hostname: func() (string, error) { return "node-a", nil }, DiskSpace: func(string) (host.Space, error) { return host.Space{}, nil }, HTTP: &http.Client{}, ProbeTimeout: time.Minute, AuthnOwner: apiserver.KeepOwner}
}

func createHost(t *testing.T, name string, managed bool) {
	t.Helper()
	h := &v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.HostSpec{Roles: []string{"workload"}, Management: v1alpha1.ManagementSpec{Enabled: managed}}}
	if err := k8sClient.Create(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { k8sClient.Delete(context.Background(), h) })
}

func getHost(t *testing.T, name string) v1alpha1.Host {
	t.Helper()
	var h v1alpha1.Host
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name}, &h); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestTickReportsEtcdHealth(t *testing.T) {
	createHost(t, "node-etcd", false)
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Root = t.TempDir()
	deps.Node = "node-etcd"
	if err := os.MkdirAll(filepath.Join(deps.Root, "var/lib/k0s/pki/etcd"), 0o755); err != nil {
		t.Fatal(err)
	}
	deps.Exec = &host.FakeExec{Responses: map[string]string{
		"/usr/local/bin/k0s etcd member-list": `{"members":{"a":"https://10.0.0.1:2380"}}`,
		"/usr/local/bin/k0s kubectl --kubeconfig " + filepath.Join(deps.Root, "var/lib/k0s/pki/admin.conf") + " --request-timeout=10s get --raw /readyz/etcd": "ok",
	}}
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	if checks := getHost(t, "node-etcd").Status.Checks; checks == nil || checks.EtcdMembers != 1 || !checks.EtcdHealthy {
		t.Fatalf("checks %+v", checks)
	}
}

type hungExec struct{}

func (hungExec) Run(ctx context.Context, _ string, _ ...string) (string, error) {
	<-ctx.Done()
	return "", context.Cause(ctx)
}

func lscpuInventory(ctx context.Context, e host.Exec, root string) (v1alpha1.Inventory, error) {
	if _, err := e.Run(ctx, "lscpu", "-J"); err != nil {
		return v1alpha1.Inventory{}, err
	}
	return fakeInventory(ctx, e, root)
}

func hungNodeReads(t *testing.T) client.Client {
	t.Helper()
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	return interceptor.NewClient(watching, interceptor.Funcs{Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Node); ok {
			<-ctx.Done()
			return context.Cause(ctx)
		}
		return inner.Get(ctx, key, obj, opts...)
	}})
}

func TestTickBoundsHungProbes(t *testing.T) {
	createHost(t, "node-hung", false)
	createNode(t, "node-hung", "10.0.0.13")
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Root = t.TempDir()
	deps.Node = "node-hung"
	deps.Inventory = lscpuInventory
	if err := os.MkdirAll(filepath.Join(deps.Root, "var/lib/k0s/pki/etcd"), 0o755); err != nil {
		t.Fatal(err)
	}
	deps.Exec = &host.FakeExec{Responses: map[string]string{
		"lscpu -J":                                    "{}",
		"/usr/local/bin/k0s status -o json":           `{"Version":"v1.36.3+k0s.0"}`,
		"timedatectl show -p NTPSynchronized --value": "yes\n",
		"/usr/local/bin/k0s etcd member-list":         `{"members":{"a":"https://10.0.0.1:2380","b":"https://10.0.0.2:2380","c":"https://10.0.0.3:2380"}}`,
		"/usr/local/bin/k0s kubectl --kubeconfig " + filepath.Join(deps.Root, "var/lib/k0s/pki/admin.conf") + " --request-timeout=10s get --raw /readyz/etcd": "ok",
	}}
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	if status := getHost(t, "node-hung").Status; status.K0sVersion == "" || !status.Checks.TimeSynced || status.Checks.EtcdMembers != 3 || !status.Checks.EtcdHealthy || status.Inventory.CPU.Cores != 4 {
		t.Fatalf("the first tick must report good facts: %+v %+v", status, status.Checks)
	}
	deps.Exec = hungExec{}
	deps.ProbeTimeout = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := Tick(ctx, hungNodeReads(t), deps); err == nil || err.Error() != "timed out after 50ms" {
		t.Fatalf("hung probes must stop at their limit and not hold the tick: %v", err)
	}
	status := getHost(t, "node-hung").Status
	if status.K0sVersion != "" || status.Checks.TimeSynced || status.Checks.EtcdMembers != 0 || status.Checks.EtcdHealthy {
		t.Fatalf("a probe that timed out must report unknown, not the last value: %+v %+v", status, status.Checks)
	}
	if status.Inventory.CPU.Cores != 4 {
		t.Fatalf("an inventory that timed out keeps the last inventory: %+v", status.Inventory)
	}
}

func TestTickWritesInventoryOnly(t *testing.T) {
	createHost(t, "node-a", false)
	exec := &host.FakeExec{}
	if err := Tick(context.Background(), k8sClient, newDeps(exec, time.Now())); err != nil {
		t.Fatal(err)
	}
	h := getHost(t, "node-a")
	if h.Status.Inventory.CPU.Cores != 4 || h.Status.Inventory.MemoryBytes != 1<<30 {
		t.Fatalf("inventory %+v", h.Status.Inventory)
	}
	if v1alpha1.IsConditionTrue(h.Status.Conditions, v1alpha1.ConditionManagementApplied) {
		t.Fatal("management must not be applied")
	}
	if changes := hostChanges(exec.Calls); len(changes) != 0 {
		t.Fatalf("no host command may change the host when management is off: %v", changes)
	}
}

var readOnlyFacts = []string{"/usr/local/bin/k0s status -o json", "timedatectl show -p NTPSynchronized --value", "/usr/local/bin/k0s etcd member-list"}

func hostChanges(calls []string) []string {
	var changes []string
	for _, call := range calls {
		if !slices.Contains(readOnlyFacts, call) {
			changes = append(changes, call)
		}
	}
	return changes
}

func TestTickReportsHostFacts(t *testing.T) {
	createHost(t, "node-a", false)
	exec := &host.FakeExec{Responses: map[string]string{"/usr/local/bin/k0s status -o json": `{"Version":"v1.36.3+k0s.0"}`, "/usr/local/bin/k0s version": "v1.36.2+k0s.0\n", "timedatectl show -p NTPSynchronized --value": "yes\n"}}
	deps := newDeps(exec, time.Now())
	deps.Version = "v0.3.0"
	deps.Hostname = func() (string, error) { return "Node-A", nil }
	deps.DiskSpace = func(string) (host.Space, error) { return host.Space{FreeBytes: 42 << 30, SizeBytes: 100 << 30}, nil }
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	status := getHost(t, "node-a").Status
	if status.AgentVersion != "v0.3.0" || status.K0sVersion != "v1.36.3+k0s.0" || status.Hostname != "node-a" {
		t.Fatalf("versions and hostname: %+v", status)
	}
	if status.Checks == nil || !status.Checks.TimeSynced || status.Checks.VarLibFreeBytes != 42<<30 || status.Checks.VarLibSizeBytes != 100<<30 {
		t.Fatalf("checks %+v", status.Checks)
	}
}

func createNode(t *testing.T, name, internalIP string) {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := k8sClient.Create(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { k8sClient.Delete(context.Background(), node) })
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeHostName, Address: name}, {Type: corev1.NodeInternalIP, Address: internalIP}}
	if err := k8sClient.Status().Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
}

func TestTickOmitsAppliedWhenUnmanaged(t *testing.T) {
	createHost(t, "node-a", false)
	if err := Tick(context.Background(), k8sClient, newDeps(&host.FakeExec{}, time.Now())); err != nil {
		t.Fatal(err)
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("Host"))
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: "node-a"}, live); err != nil {
		t.Fatal(err)
	}
	if applied, found, _ := unstructured.NestedFieldNoCopy(live.Object, "status", "applied"); found {
		t.Fatalf("status.applied must be absent for an unmanaged host, got %v", applied)
	}
}

func createCluster(t *testing.T, spec v1alpha1.ClusterSpec) {
	t.Helper()
	spec.API = v1alpha1.APISpec{VIP: "10.0.0.10", VIPMode: "arp"}
	cluster := &v1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ClusterName}, Spec: spec}
	if err := k8sClient.Create(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { k8sClient.Delete(context.Background(), cluster) })
}

func updateCluster(t *testing.T, change func(*v1alpha1.ClusterSpec)) {
	t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cluster v1alpha1.Cluster
		if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ClusterName}, &cluster); err != nil {
			return err
		}
		change(&cluster.Spec)
		return k8sClient.Update(context.Background(), &cluster)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func managedEnv(t *testing.T, node string) (Deps, *host.FakeExec) {
	t.Helper()
	createHost(t, node, true)
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"sysctl -p ": "", "modprobe ": ""}}
	deps := newDeps(exec, time.Now())
	deps.Node = node
	deps.Root = t.TempDir()
	return deps, exec
}

func tickHost(t *testing.T, deps Deps) v1alpha1.Host {
	t.Helper()
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	return getHost(t, deps.Node)
}

func TestTickAppliesTheClusterConfigWhenManaged(t *testing.T) {
	createCluster(t, v1alpha1.ClusterSpec{})
	deps, exec := managedEnv(t, "node-apply")
	h := tickHost(t, deps)
	if !v1alpha1.IsConditionTrue(h.Status.Conditions, v1alpha1.ConditionManagementApplied) {
		t.Fatalf("conditions %+v", h.Status.Conditions)
	}
	if h.Status.Applied == nil || h.Status.Applied.InputHash == "" {
		t.Fatalf("applied %+v", h.Status.Applied)
	}
	want := []string{"modules", "sysctls", "tenantLegs", "containerdMirrors", "containerdDevices", "containerdAppArmor", "lvmFilter"}
	var names []string
	for _, step := range h.Status.Applied.Steps {
		names = append(names, step.Name)
	}
	if !slices.Equal(names, want) {
		t.Fatalf("applied steps %v, want %v", names, want)
	}
	calls := len(hostChanges(exec.Calls))
	restarted := deps
	tickHost(t, restarted)
	if len(hostChanges(exec.Calls)) != calls {
		t.Fatalf("a second tick with the same input must not apply again: %v", hostChanges(exec.Calls))
	}
}

func TestTickAppliesAgainWhenTheInputChanges(t *testing.T) {
	createCluster(t, v1alpha1.ClusterSpec{})
	deps, _ := managedEnv(t, "node-input")
	first := tickHost(t, deps).Status.Applied.InputHash
	updateCluster(t, func(spec *v1alpha1.ClusterSpec) { spec.Registry.Mirror = "https://m.example" })
	second := tickHost(t, deps).Status.Applied.InputHash
	if first == second {
		t.Fatal("a new mirror must be applied")
	}
	hosts, err := os.ReadFile(filepath.Join(deps.Root, "etc", "k0s", "containerd.d", "certs.d", "_default", "hosts.toml"))
	if err != nil || !strings.Contains(string(hosts), "https://m.example") {
		t.Fatalf("hosts.toml %q %v", hosts, err)
	}
	deps.Version = "next"
	if third := tickHost(t, deps).Status.Applied.InputHash; third == second {
		t.Fatal("a new release of the agent must apply again")
	}
}

// The guard is a firewall: an agent that cannot read the Cluster must not
// take an empty Cluster for one without tenant legs.
func TestTickKeepsTheHostWhenTheClusterCannotBeRead(t *testing.T) {
	deps, exec := legsGuardEnv(t, "node-keep")
	before := tickHost(t, deps).Status.Applied
	var cluster v1alpha1.Cluster
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Delete(context.Background(), &cluster); err != nil {
		t.Fatal(err)
	}
	exec.Calls = nil
	deps.Version = "next"
	h := tickHost(t, deps)
	cond := requireCondition(t, "node-keep", v1alpha1.ConditionManagementApplied)
	if cond.Status != metav1.ConditionFalse || cond.Reason != "ClusterUnreadable" {
		t.Fatalf("condition %+v", cond)
	}
	if h.Status.Applied == nil || h.Status.Applied.InputHash != before.InputHash {
		t.Fatalf("applied must stay: %+v", h.Status.Applied)
	}
	if changes := hostChanges(exec.Calls); len(changes) != 0 {
		t.Fatalf("the host must stay as it is: %v", changes)
	}
	for _, path := range []string{"etc/bedrock/tenant-legs.nft", "etc/systemd/system/bedrock-tenant-legs.service"} {
		if _, err := os.Stat(filepath.Join(deps.Root, path)); err != nil {
			t.Fatalf("the guard must stay: %v", err)
		}
	}
}

func TestRunAppliesAChangeOfTheClusterAtOnce(t *testing.T) {
	createCluster(t, v1alpha1.ClusterSpec{})
	deps, _ := managedEnv(t, "node-watch")
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, watching, deps) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	hashOf := func() string {
		if applied := getHost(t, "node-watch").Status.Applied; applied != nil {
			return applied.InputHash
		}
		return ""
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timeout: %s", what)
			}
		}
	}
	waitFor("the first apply", func() bool { return hashOf() != "" })
	first := hashOf()
	updateCluster(t, func(spec *v1alpha1.ClusterSpec) { spec.Registry.Mirror = "https://m.example" })
	waitFor("the apply of the new mirror, with an interval of one hour", func() bool { return hashOf() != first })
}

func TestApplyStatusKeepsOtherManagersFields(t *testing.T) {
	createHost(t, "node-a", false)
	h := getHost(t, "node-a")
	h.Status.KubernetesVersion = "v1.36.3"
	if err := k8sClient.Status().Update(context.Background(), &h); err != nil {
		t.Fatal(err)
	}
	if err := ApplyStatus(context.Background(), k8sClient, "node-a", v1alpha1.HostStatus{Inventory: v1alpha1.Inventory{MemoryBytes: 42}}); err != nil {
		t.Fatal(err)
	}
	h = getHost(t, "node-a")
	if h.Status.KubernetesVersion != "v1.36.3" || h.Status.Inventory.MemoryBytes != 42 {
		t.Fatalf("status %+v", h.Status)
	}
}

func enableManagement(t *testing.T, name string) {
	t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		h := getHost(t, name)
		h.Spec.Management.Enabled = true
		return k8sClient.Update(context.Background(), &h)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func requireCondition(t *testing.T, name, conditionType string) metav1.Condition {
	t.Helper()
	h := getHost(t, name)
	cond := apimeta.FindStatusCondition(h.Status.Conditions, conditionType)
	if cond == nil {
		t.Fatalf("no %s condition in %+v", conditionType, h.Status.Conditions)
	}
	return *cond
}

func backdateConditions(t *testing.T, name string, at time.Time) {
	t.Helper()
	h := getHost(t, name)
	for i := range h.Status.Conditions {
		h.Status.Conditions[i].LastTransitionTime = metav1.NewTime(at)
	}
	if err := k8sClient.Status().Update(context.Background(), &h); err != nil {
		t.Fatal(err)
	}
}

func TestTickKeepsTransitionTimeUntilStatusChanges(t *testing.T) {
	createHost(t, "node-stable", false)
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"sysctl -p ": "", "modprobe ": ""}}
	deps := newDeps(exec, time.Now())
	deps.Node = "node-stable"
	deps.Root = t.TempDir()
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	backdated := time.Now().Add(-time.Hour).Truncate(time.Second).UTC()
	backdateConditions(t, "node-stable", backdated)
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	cond := requireCondition(t, "node-stable", v1alpha1.ConditionManagementApplied)
	if cond.Reason != "ManagementDisabled" || !cond.LastTransitionTime.Time.Equal(backdated) {
		t.Fatalf("transition time must survive an unchanged condition: %+v", cond)
	}
	enableManagement(t, "node-stable")
	createCluster(t, v1alpha1.ClusterSpec{})
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	cond = requireCondition(t, "node-stable", v1alpha1.ConditionManagementApplied)
	if cond.Status != metav1.ConditionTrue || cond.LastTransitionTime.Time.Equal(backdated) {
		t.Fatalf("a status flip must move the transition time: %+v", cond)
	}
}

func TestTickReportsFirstFailedStep(t *testing.T) {
	createHost(t, "node-failing", true)
	createCluster(t, v1alpha1.ClusterSpec{})
	exec := &host.FakeExec{
		Responses:        map[string]string{"modprobe kvm": ""},
		ResponsePrefixes: map[string]string{"sysctl -p ": "", "modprobe ": ""},
		Errors:           map[string]error{"modprobe kvm": errors.New("module not found")},
	}
	deps := newDeps(exec, time.Now())
	deps.Node = "node-failing"
	deps.Root = t.TempDir()
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	cond := requireCondition(t, "node-failing", v1alpha1.ConditionManagementApplied)
	if cond.Status != metav1.ConditionFalse || cond.Reason != "StepFailed" || cond.Message != "modules: kvm: module not found" {
		t.Fatalf("condition %+v", cond)
	}
}

func TestTickReturnsInventoryErrorAndStillWritesStatus(t *testing.T) {
	createHost(t, "node-noinv", false)
	gather := errors.New("gather failed")
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Node = "node-noinv"
	deps.Inventory = func(context.Context, host.Exec, string) (v1alpha1.Inventory, error) {
		return v1alpha1.Inventory{}, gather
	}
	if err := Tick(context.Background(), k8sClient, deps); !errors.Is(err, gather) {
		t.Fatalf("err %v", err)
	}
	cond := requireCondition(t, "node-noinv", v1alpha1.ConditionManagementApplied)
	if cond.Status != metav1.ConditionFalse || cond.Reason != "ManagementDisabled" {
		t.Fatalf("condition %+v", cond)
	}
}

type flakyWatchClient struct {
	client.WithWatch
	failures  *atomic.Int32
	successes *atomic.Int32
}

func (f flakyWatchClient) Watch(ctx context.Context, list client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
	if f.failures.Add(-1) >= 0 {
		return nil, errors.New("no matching kind")
	}
	w, err := f.WithWatch.Watch(ctx, list, opts...)
	if err == nil {
		f.successes.Add(1)
	}
	return w, err
}

func TestRunRetriesTheWatchUntilItSucceeds(t *testing.T) {
	createHost(t, "node-a", false)
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	var failures, successes atomic.Int32
	failures.Store(2)
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Root = t.TempDir()
	deps.Interval = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, flakyWatchClient{WithWatch: watching, failures: &failures, successes: &successes}, deps)
	}()
	deadline := time.After(5 * time.Second)
	for successes.Load() < 2 {
		select {
		case err := <-done:
			t.Fatalf("Run returned before the watch succeeded: %v", err)
		case <-deadline:
			t.Fatalf("watch never succeeded, successes %d", successes.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type closedResultWatch struct{}

func (closedResultWatch) Stop() {}

func (closedResultWatch) ResultChan() <-chan watch.Event {
	events := make(chan watch.Event)
	close(events)
	return events
}

type closingWatchClient struct {
	client.WithWatch
	calls *atomic.Int32
}

func (c closingWatchClient) Watch(context.Context, client.ObjectList, ...client.ListOption) (watch.Interface, error) {
	c.calls.Add(1)
	return closedResultWatch{}, nil
}

func TestRunWaitsATickBeforeRewatching(t *testing.T) {
	createHost(t, "node-a", false)
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Root = t.TempDir()
	deps.Interval = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, closingWatchClient{WithWatch: watching, calls: &calls}, deps) }()
	time.Sleep(500 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got := calls.Load()
	if got < 2 {
		t.Fatalf("watch calls %d, the fake watch was never used", got)
	}
	if got > 36 {
		t.Fatalf("watch calls %d, a closed watch must wait a tick before the next attempt", got)
	}
}

func legsGuardEnv(t *testing.T, node string) (Deps, *host.FakeExec) {
	t.Helper()
	createHost(t, node, true)
	createCluster(t, v1alpha1.ClusterSpec{TenantLegs: []v1alpha1.TenantLegSpec{{Interface: "br-public.30", AllowSources: []string{"100.65.0.1/32"}}}})
	exec := &host.FakeExec{
		Responses:        map[string]string{"nft list table inet bedrock_legs": "table inet bedrock_legs {\n}\n"},
		ResponsePrefixes: map[string]string{"systemctl ": "", "nft ": "", "sysctl -p ": "", "modprobe ": ""},
	}
	deps := newDeps(exec, time.Now())
	deps.Node = node
	deps.Root = t.TempDir()
	return deps, exec
}

func countCalls(exec *host.FakeExec, call string) int {
	n := 0
	for _, c := range exec.Calls {
		if c == call {
			n++
		}
	}
	return n
}

func TestTickRepairsTheLegsGuardAtTheSameGeneration(t *testing.T) {
	deps, exec := legsGuardEnv(t, "node-guard-a")
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	restart := "systemctl restart bedrock-tenant-legs.service"
	reload := "systemctl daemon-reload"
	restarts, reloads := countCalls(exec, restart), countCalls(exec, reload)
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	if countCalls(exec, restart) != restarts || countCalls(exec, reload) != reloads {
		t.Fatalf("an intact guard needs no action: %v", exec.Calls)
	}
	exec.Responses["nft list table inet bedrock_legs"] = "table inet bedrock_legs {\n\tchain other {\n\t}\n}\n"
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	if countCalls(exec, restart) != restarts+1 || countCalls(exec, reload) != reloads {
		t.Fatalf("a changed table must be loaded again without a new apply: %v", exec.Calls)
	}
}

func TestTickReportsAGuardThatCannotBeRepaired(t *testing.T) {
	deps, exec := legsGuardEnv(t, "node-guard-b")
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	exec.Responses["nft list table inet bedrock_legs"] = "table inet bedrock_legs {\n\tchain other {\n\t}\n}\n"
	exec.Errors = map[string]error{"systemctl restart bedrock-tenant-legs.service": errors.New("unit failed")}
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	cond := requireCondition(t, "node-guard-b", v1alpha1.ConditionManagementApplied)
	if cond.Status != metav1.ConditionFalse || cond.Reason != "GuardFailed" {
		t.Fatalf("condition %+v", cond)
	}
}

func TestOnlyReportsChangedWakesForSpecAndFencingChanges(t *testing.T) {
	before := &v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}
	changed := before.DeepCopy()
	changed.Spec.Management.Enabled = true
	if onlyReportsChanged(before, changed) {
		t.Fatal("a spec change must wake the agent")
	}
	fenced := before.DeepCopy()
	fenced.Status.Fencing = &v1alpha1.HostFencingStatus{Phase: v1alpha1.FencePhaseSuspected}
	if onlyReportsChanged(before, fenced) || onlyReportsChanged(nil, before) {
		t.Fatal("other status changes and the first event must wake the agent")
	}
}

// Round 5: the agent of e2e-0 wrote its Host every 1.4 s, and each write
// woke it again, because the free space of /var/lib (etcd, containerd)
// differed on every read; the loop ran back to back and the agent used
// more than one core. Its own reports must not wake it.
func TestOnlyReportsChangedIgnoresTheOwnReportsOfTheAgent(t *testing.T) {
	reported := metav1.Now()
	before := &v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: "node-a", ResourceVersion: "1"}, Status: v1alpha1.HostStatus{
		Checks:    &v1alpha1.HostChecks{VarLibFreeBytes: 42 << 30, TimeSynced: true},
		Inventory: v1alpha1.Inventory{MemoryBytes: 8 << 30},
	}}
	written := before.DeepCopy()
	written.ResourceVersion = "2"
	written.Status.Checks.VarLibFreeBytes -= 4096
	written.Status.Inventory.MemoryBytes = 16 << 30
	written.Status.ReportedAt = &reported
	if !onlyReportsChanged(before, written) {
		t.Fatal("the own status write of the agent must not wake it")
	}
	labelled := written.DeepCopy()
	labelled.Labels = map[string]string{"a": "b"}
	conditioned := written.DeepCopy()
	conditioned.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionManagementApplied, Status: metav1.ConditionTrue}}
	if onlyReportsChanged(written, labelled) || onlyReportsChanged(written, conditioned) {
		t.Fatal("metadata and other status changes must wake the agent")
	}
}

// F-shutdown-linger: a worker gets the new agent after K0sUpdate and has no
// K0sReconfigure step, so the agent writes the k0s drop-in when it starts.
func TestRunAddsTheK0sShutdownDropIn(t *testing.T) {
	createHost(t, "node-a", false)
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	deps := newDeps(&host.FakeExec{Responses: map[string]string{"systemctl daemon-reload": ""}}, time.Now())
	deps.Root = t.TempDir()
	writeFixtureFile(t, filepath.Join(deps.Root, "etc/systemd/system/k0sworker.service"), "[Service]\nKillMode=process\n")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, watching, deps) }()
	dropIn := filepath.Join(deps.Root, "etc/systemd/system/k0sworker.service.d/zz-bedrock-shutdown.conf")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if raw, err := os.ReadFile(dropIn); err == nil && strings.Contains(string(raw), "ExecStopPost=-"+host.LeftoverKillCommand) {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("no k0s drop-in at %s", dropIn)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
